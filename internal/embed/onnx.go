package embed

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	ort "github.com/yalue/onnxruntime_go"
)

// ONNX runs a local transformer embedding model (sentence-transformers
// style: BERT/MiniLM/BGE/E5/GTE exported to ONNX) through the onnxruntime
// shared library. Nothing leaves the machine; the runtime library and the
// model files are provided by the user (see README).
type ONNX struct {
	name        string
	sess        *ort.DynamicAdvancedSession
	tok         *WordPiece
	maxLen      int
	inputs      []string
	output      string
	pooled      bool // output is already a sentence embedding
	pooling     string
	queryPrefix string
	docPrefix   string
	dim         int
	mu          sync.Mutex // guards dim discovery
}

// ONNXOptions configure the ONNX embedder.
type ONNXOptions struct {
	Model, Tokenizer, Runtime string
	MaxSeqLen                 int
	Pooling                   string // "cls" or "mean" (default: mean)
	QueryPrefix, DocPrefix    string
}

var ortOnce sync.Once
var ortErr error

// NewONNX loads the runtime, the model and the tokenizer.
func NewONNX(o ONNXOptions) (*ONNX, error) {
	if o.Model == "" || o.Tokenizer == "" {
		return nil, fmt.Errorf("onnx embedder needs \"model\" and \"tokenizer\" paths")
	}
	if o.Runtime == "" {
		return nil, fmt.Errorf("onnx embedder needs the onnxruntime shared library: set embedder.runtime or $ONNXRUNTIME_LIB")
	}
	ortOnce.Do(func() {
		ort.SetSharedLibraryPath(o.Runtime)
		ortErr = ort.InitializeEnvironment()
	})
	if ortErr != nil {
		return nil, fmt.Errorf("onnxruntime (%s): %w", o.Runtime, ortErr)
	}
	tok, err := LoadWordPiece(o.Tokenizer)
	if err != nil {
		return nil, err
	}
	ins, outs, err := ort.GetInputOutputInfo(o.Model)
	if err != nil {
		return nil, fmt.Errorf("model %s: %w", o.Model, err)
	}
	e := &ONNX{tok: tok, maxLen: o.MaxSeqLen, queryPrefix: o.QueryPrefix, docPrefix: o.DocPrefix, pooling: strings.ToLower(o.Pooling)}
	if e.maxLen <= 0 {
		e.maxLen = 256
	}
	if e.pooling == "" {
		e.pooling = "mean"
	}
	for _, in := range ins {
		switch in.Name {
		case "input_ids", "attention_mask", "token_type_ids":
			e.inputs = append(e.inputs, in.Name)
		default:
			return nil, fmt.Errorf("model %s: unsupported input %q (expected input_ids/attention_mask/token_type_ids)", o.Model, in.Name)
		}
	}
	for _, out := range outs {
		if out.Name == "sentence_embedding" || out.Name == "sentence_embeddings" {
			e.output, e.pooled = out.Name, true
			break
		}
	}
	if e.output == "" {
		for _, out := range outs {
			if out.Name == "last_hidden_state" || out.Name == "token_embeddings" {
				e.output = out.Name
				break
			}
		}
	}
	if e.output == "" && len(outs) > 0 {
		e.output = outs[0].Name
	}
	e.sess, err = ort.NewDynamicAdvancedSession(o.Model, e.inputs, []string{e.output}, nil)
	if err != nil {
		return nil, fmt.Errorf("model %s: %w", o.Model, err)
	}
	// the name identifies model contents + settings, so swapping models
	// triggers a re-embed of the index
	h := sha256.New()
	if f, err := os.Open(o.Model); err == nil {
		io.CopyN(h, f, 1<<20)
		f.Close()
	}
	fmt.Fprintf(h, "|%d|%s|%s|%s", e.maxLen, e.pooling, o.DocPrefix, o.QueryPrefix)
	e.name = "onnx-" + strings.TrimSuffix(filepath.Base(filepath.Dir(o.Model)), "onnx") + "-" + hex.EncodeToString(h.Sum(nil)[:6])
	if v, err := e.embedBatch([]string{"probe"}); err == nil && len(v) == 1 {
		e.dim = len(v[0])
	} else if err != nil {
		return nil, fmt.Errorf("model %s: test inference failed: %w", o.Model, err)
	}
	return e, nil
}

func (e *ONNX) Name() string { return e.name }
func (e *ONNX) Dim() int     { return e.dim }

// Embed embeds a document text.
func (e *ONNX) Embed(text string) []float32 {
	v, err := e.embedBatch([]string{e.docPrefix + text})
	if err != nil || len(v) == 0 {
		return make([]float32, e.dim)
	}
	return v[0]
}

// EmbedQuery embeds a search query (with the query prefix).
func (e *ONNX) EmbedQuery(text string) []float32 {
	v, err := e.embedBatch([]string{e.queryPrefix + text})
	if err != nil || len(v) == 0 {
		return make([]float32, e.dim)
	}
	return v[0]
}

// EmbedBatch embeds many document texts at once.
func (e *ONNX) EmbedBatch(texts []string) [][]float32 {
	const batch = 16
	out := make([][]float32, 0, len(texts))
	for i := 0; i < len(texts); i += batch {
		chunk := texts[i:min(i+batch, len(texts))]
		in := make([]string, len(chunk))
		for j, t := range chunk {
			in[j] = e.docPrefix + t
		}
		v, err := e.embedBatch(in)
		if err != nil {
			for range chunk {
				out = append(out, make([]float32, e.dim))
			}
			continue
		}
		out = append(out, v...)
	}
	return out
}

func (e *ONNX) embedBatch(texts []string) ([][]float32, error) {
	enc := make([][]int64, len(texts))
	seq := 0
	for i, t := range texts {
		enc[i] = e.tok.Encode(t, e.maxLen)
		seq = max(seq, len(enc[i]))
	}
	b := int64(len(texts))
	ids := make([]int64, int(b)*seq)
	mask := make([]int64, int(b)*seq)
	types := make([]int64, int(b)*seq)
	for i, ts := range enc {
		for j := 0; j < seq; j++ {
			if j < len(ts) {
				ids[i*seq+j] = ts[j]
				mask[i*seq+j] = 1
			} else {
				ids[i*seq+j] = e.tok.pad
			}
		}
	}
	shape := ort.NewShape(b, int64(seq))
	var inputs []ort.Value
	defer func() {
		for _, v := range inputs {
			v.Destroy()
		}
	}()
	for _, name := range e.inputs {
		var data []int64
		switch name {
		case "input_ids":
			data = ids
		case "attention_mask":
			data = mask
		default:
			data = types
		}
		t, err := ort.NewTensor(shape, data)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, t)
	}
	outputs := []ort.Value{nil}
	if err := e.sess.Run(inputs, outputs); err != nil {
		return nil, err
	}
	defer outputs[0].Destroy()
	t, ok := outputs[0].(*ort.Tensor[float32])
	if !ok {
		return nil, fmt.Errorf("unexpected output type %T", outputs[0])
	}
	data := t.GetData()
	dims := t.GetShape()
	res := make([][]float32, b)
	if e.pooled || len(dims) == 2 {
		d := int(dims[len(dims)-1])
		for i := range res {
			res[i] = l2(append([]float32(nil), data[i*d:(i+1)*d]...))
		}
		return res, nil
	}
	if len(dims) != 3 {
		return nil, fmt.Errorf("unexpected output shape %v", dims)
	}
	s, d := int(dims[1]), int(dims[2])
	for i := range res {
		v := make([]float32, d)
		if e.pooling == "cls" {
			copy(v, data[i*s*d:i*s*d+d])
		} else {
			n := float32(0)
			for j := 0; j < s; j++ {
				if mask[i*seq+j] == 0 {
					continue
				}
				n++
				row := data[(i*s+j)*d : (i*s+j+1)*d]
				for k := range v {
					v[k] += row[k]
				}
			}
			if n > 0 {
				for k := range v {
					v[k] /= n
				}
			}
		}
		res[i] = l2(v)
	}
	return res, nil
}

func l2(v []float32) []float32 {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	if s > 0 {
		n := float32(1 / math.Sqrt(s))
		for i := range v {
			v[i] *= n
		}
	}
	return v
}
