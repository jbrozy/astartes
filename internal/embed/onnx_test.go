package embed

import (
	"os"
	"testing"
)

// Runs only when a local model is available:
//
//	ASTARTES_TEST_MODEL=dir-with-model.onnx-and-tokenizer.json ONNXRUNTIME_LIB=/path/libonnxruntime.dylib go test ./internal/embed
func TestONNX(t *testing.T) {
	dir, lib := os.Getenv("ASTARTES_TEST_MODEL"), os.Getenv("ONNXRUNTIME_LIB")
	if dir == "" || lib == "" {
		t.Skip("set ASTARTES_TEST_MODEL and ONNXRUNTIME_LIB")
	}
	tok, err := LoadWordPiece(dir + "/tokenizer.json")
	if err != nil {
		t.Fatal(err)
	}
	// bert-base-uncased ids: [CLS] hello world ! [SEP]
	got := tok.Encode("Hello World!", 32)
	want := []int64{101, 7592, 2088, 999, 102}
	if len(got) != len(want) {
		t.Fatalf("ids %v want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("ids %v want %v", got, want)
		}
	}
	e, err := NewONNX(ONNXOptions{Model: dir + "/model.onnx", Tokenizer: dir + "/tokenizer.json", Runtime: lib, Pooling: "cls",
		QueryPrefix: "Represent this sentence for searching relevant passages: "})
	if err != nil {
		t.Fatal(err)
	}
	if e.Dim() != 384 {
		t.Errorf("dim %d", e.Dim())
	}
	q := e.EmbedQuery("where are memory buffers grown when full")
	docs := e.EmbedBatch([]string{
		"function grow: reallocates the buffer to a larger capacity",
		"class EventBus dispatches events to subscribed handlers",
		"trait Backend: something that can persist bytes",
	})
	s0, s1, s2 := Cosine(q, docs[0]), Cosine(q, docs[1]), Cosine(q, docs[2])
	t.Logf("scores: grow=%.3f bus=%.3f backend=%.3f", s0, s1, s2)
	if !(s0 > s1 && s0 > s2) {
		t.Errorf("semantic ranking wrong: %.3f %.3f %.3f", s0, s1, s2)
	}
}
