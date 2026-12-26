package embed

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func fakeOllama(t *testing.T, inputs *[]string, fail *bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/tags", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"models":[{"name":"m:latest","digest":"0123456789abcdef"}]}`)
	})
	mux.HandleFunc("GET /api/ps", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"models":[{"name":"m:latest","size":200,"size_vram":100}]}`)
	})
	mux.HandleFunc("POST /api/embed", func(w http.ResponseWriter, r *http.Request) {
		if *fail {
			http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
			return
		}
		var req struct{ Input []string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		*inputs = append(*inputs, req.Input...)
		out := make([][]float32, len(req.Input))
		for i := range out {
			out[i] = []float32{3, 4}
		}
		json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func TestOllama(t *testing.T) {
	var inputs []string
	fail := false
	s := fakeOllama(t, &inputs, &fail)
	e, err := NewOllama(OllamaOptions{Model: "m", URL: s.URL, QueryPrefix: "q: ", DocPrefix: "d: "})
	if err != nil {
		t.Fatal(err)
	}
	if e.Dim() != 2 || !strings.Contains(e.Name(), "0123456789ab") || e.Device() != "50% GPU" {
		t.Errorf("dim %d, name %q, device %q", e.Dim(), e.Name(), e.Device())
	}
	inputs = nil
	texts := make([]string, 70) // more than one batch
	for i := range texts {
		texts[i] = fmt.Sprint(i)
	}
	v, err := EmbedAll(e, texts)
	if err != nil || len(v) != 70 || v[69][0] != 0.6 {
		t.Fatalf("batch: %d vectors, err %v", len(v), err)
	}
	EmbedQuery(e, "x")
	if inputs[0] != "d: 0" || inputs[69] != "d: 69" || inputs[70] != "q: x" {
		t.Errorf("prefixes: %q %q %q", inputs[0], inputs[69], inputs[70])
	}
	fail = true
	if _, err := EmbedAll(e, texts); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("want server error, got %v", err)
	}
	if _, err := NewOllama(OllamaOptions{Model: "other", URL: s.URL}); err == nil || !strings.Contains(err.Error(), "ollama pull other") {
		t.Errorf("want pull hint, got %v", err)
	}
}

func TestOllamaURL(t *testing.T) {
	for in, want := range map[string]string{
		"":                     "http://127.0.0.1:11434",
		"0.0.0.0":              "http://127.0.0.1:11434",
		":9000":                "http://127.0.0.1:9000",
		"gpu-box":              "http://gpu-box:11434",
		"http://gpu-box:8080/": "http://gpu-box:8080",
		"https://gpu.example":  "https://gpu.example",
		"[::1]:9000":           "http://[::1]:9000",
	} {
		if got, err := ollamaURL(in); err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
}
