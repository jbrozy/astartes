package embed

import "github.com/astartes/astartes/internal/config"

// New creates the embedder described by the configuration.
func New(c config.Embedder) (Embedder, error) {
	if c.Type == "onnx" {
		return NewONNX(ONNXOptions{Model: c.Model, Tokenizer: c.Tokenizer, Runtime: c.Runtime, MaxSeqLen: c.MaxSeqLen,
			Pooling: c.Pooling, QueryPrefix: c.QueryPrefix, DocPrefix: c.DocPrefix})
	}
	return NewHashing(c.Dim), nil
}
