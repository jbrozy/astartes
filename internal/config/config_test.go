package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestModelPathOrName(t *testing.T) {
	root := t.TempDir()
	for typ, want := range map[string]string{
		"onnx":   filepath.Join(root, "org/model"),
		"ollama": "org/model", // a name, not a path
	} {
		os.WriteFile(filepath.Join(root, FileName), []byte(`{"embedder":{"type":"`+typ+`","model":"org/model"}}`), 0o644)
		c, err := Load(root)
		if err != nil || c.Embedder.Model != want {
			t.Errorf("%s: model %q, err %v; want %q", typ, c.Embedder.Model, err, want)
		}
	}
}
